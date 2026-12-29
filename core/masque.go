package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

type MasquePlan struct {
	Recovery   func() (*Launch, ReplanFunc, error)
	IPv4, IPv6 netip.Addr
	Enabled    func() bool
}

type MasqueProof struct {
	IPv4, IPv6, UDP4, UDP6 time.Duration
}

func (p MasqueProof) Ready() bool {
	return p.IPv4 > 0 && p.IPv6 > 0 && p.UDP4 > 0 && p.UDP6 > 0
}

func matchMasqueExit(body []byte, want netip.Addr) bool {
	found := false
	for line := range bytes.Lines(body) {
		value, ok := bytes.CutPrefix(line, []byte("ip="))
		if !ok {
			continue
		}
		addr, err := netip.ParseAddr(string(bytes.TrimSpace(value)))
		if err != nil || found || addr != want {
			return false
		}
		found = true
	}
	return found
}

func masqueExit(ctx context.Context, port int, want netip.Addr) time.Duration {
	start := time.Now()
	c := legEgressClient(fmt.Sprintf("127.0.0.1:%d", port), 4*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://one.one.one.one/cdn-cgi/trace", nil)
	if err != nil {
		return 0
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(body) > 4096 || !matchMasqueExit(body, want) {
		return 0
	}
	return time.Since(start)
}

func masqueEcho(ctx context.Context, port, size int) time.Duration {
	start := time.Now()
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return 0
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	payload := make([]byte, size)
	if _, err := rand.Read(payload); err != nil {
		return 0
	}
	copy(payload, "mole-ip-1")
	buf := make([]byte, size+1)
	for _, d := range []time.Duration{1200 * time.Millisecond, 1800 * time.Millisecond} {
		if ctx.Err() != nil || conn.SetDeadline(time.Now().Add(d)) != nil {
			return 0
		}
		if _, err := conn.Write(payload); err != nil {
			return 0
		}
		n, err := conn.Read(buf)
		if err == nil {
			if bytes.Equal(payload, buf[:n]) {
				return time.Since(start)
			}
			return 0
		}
	}
	return 0
}

// CheckMasque also serves the isolated pre-install check. Only the loopback
// ports change. Each test has its own fixed destination and no proxy fallback.
func CheckMasque(parent context.Context, p MasquePlan, targets [4]MasqueTarget) MasqueProof {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	var proof MasqueProof
	var wg sync.WaitGroup
	wg.Go(func() { proof.IPv4 = masqueExit(ctx, targets[0].Port, p.IPv4) })
	wg.Go(func() { proof.IPv6 = masqueExit(ctx, targets[1].Port, p.IPv6) })
	wg.Go(func() { proof.UDP4 = masqueEcho(ctx, targets[2].Port, 1252) })
	wg.Go(func() { proof.UDP6 = masqueEcho(ctx, targets[3].Port, 1232) })
	wg.Wait()
	return proof
}

func masqueSelection(primary bool) (selector, fallback string) {
	if primary {
		return ProxySelectorTag, RealityLegTag
	}
	return MasqueSelector, ProxySelectorTag
}

// FollowPrimary is the hybrid relay fallback.
func (c *ClashClient) FollowPrimary() error { return c.RetireMasque(false) }

func (c *ClashClient) RetireMasque(primary bool) error {
	selector, fallback := masqueSelection(primary)
	ctx, cancel := context.WithTimeout(context.Background(), automaticSelectorTimeout)
	defer cancel()
	// A late acknowledgement can race the observation of the old value.
	// Always order an explicit rollback before checking it.
	_ = c.selectProxy(ctx, selector, fallback)
	if !c.selected(ctx, selector, fallback) {
		return fmt.Errorf("CONNECT-IP fallback unconfirmed")
	}
	return nil
}

func (s *Supervisor) recordMasque(status string) {
	s.stateMu.Lock()
	if s.primaryExit.Is4() && s.state.MasqueStatus == "active" && status == "fallback" {
		// Existing monitor sockets and in-flight samples belong to the
		// retired path. Let the next request measure REALITY afresh.
		s.tunnelClient().CloseIdleConnections()
		s.probeGeneration.Add(1)
		s.state.ResetPathEvidence()
	}
	s.state.MasqueStatus = status
	s.stateMu.Unlock()
}

// Never inherit an approval from a previous process. If a PUT races a
// network change, reconcile using a fresh local context and a readback.
func (s *Supervisor) confirmMasque(parent context.Context, p MasqueProof, current func() bool) error {
	ctx, cancel := context.WithTimeout(parent, automaticSelectorTimeout)
	defer cancel()
	selector, fallback := masqueSelection(s.primaryExit.Is4())
	if p.Ready() && current() && s.clash.selected(ctx, selector, fallback) && current() {
		if err := s.clash.selectProxy(ctx, selector, MasqueEndpoint); err == nil && s.clash.selected(ctx, selector, MasqueEndpoint) && ctx.Err() == nil && current() {
			s.recordMasque("active")
			return nil
		}
	}
	if err := s.clash.RetireMasque(s.primaryExit.Is4()); err != nil {
		return err
	}
	s.recordMasque("fallback")
	return nil
}

func (s *Supervisor) masqueEnabled() bool {
	if s.masque == nil || s.masque.Enabled != nil && !s.masque.Enabled() {
		return false
	}
	if s.primaryExit.Is4() {
		return utils.ReadLegMode() == utils.LegAdaptive
	}
	return s.adaptiveEnabled()
}

func (s *Supervisor) verifyPaths(ctx context.Context, plan *Launch, link uint64) error {
	if s.masque == nil {
		if s.primaryExit.Is4() {
			if err := s.waitClashReady(ctx, 4*time.Second); err != nil {
				return err
			}
			s.recordMasque("standard-engine")
			return s.verifyPrimary(ctx, link, SingboxPID())
		}
		if plan == nil {
			return nil
		}
		return s.verifyLaunch(ctx, plan, link)
	}
	if err := s.waitClashReady(ctx, 4*time.Second); err != nil {
		return err
	}
	pid := SingboxPID()
	current := func() bool {
		select {
		case <-s.stopCh:
			return false
		default:
		}
		return ctx.Err() == nil && pid != 0 && pid == SingboxPID() && link == s.linkGeneration.Load() && s.masqueEnabled()
	}
	// The optional route must not hold up a working primary for a full
	// transport timeout. Budget includes cold QUIC and both exit handshakes.
	timeout := 2 * time.Second
	if s.primaryExit.Is4() {
		timeout = 4 * time.Second
	}
	gate, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	proof := make(chan MasqueProof, 1)
	go func() {
		if current() {
			proof <- CheckMasque(gate, *s.masque, MasqueTargets())
		} else {
			proof <- MasqueProof{}
		}
	}()
	if err := s.activateLaunch(ctx, plan, link); err != nil {
		cancel()
		<-proof
		return err
	}
	p := <-proof
	s.masqueMu.Lock()
	defer s.masqueMu.Unlock()
	if err := s.confirmMasque(ctx, p, current); err != nil {
		return err
	}
	if s.primaryExit.Is4() {
		if err := s.verifyPrimary(ctx, link, pid); err != nil {
			return err
		}
	}
	s.masqueLink.Store(link)
	if plan != nil && !plan.Began.IsZero() {
		s.stateMu.Lock()
		if s.state.StartupElapsedMs > 0 {
			s.state.StartupElapsedMs = time.Since(plan.Began).Milliseconds()
		}
		s.stateMu.Unlock()
	}
	log.Printf("CONNECT-IP startup: IPv4=%t IPv6=%t UDP4=%t UDP6=%t", p.IPv4 > 0, p.IPv6 > 0, p.UDP4 > 0, p.UDP6 > 0)
	return ctx.Err()
}

// Prove the actual DNS + HTTPS path after promotion. Fixed endpoint gates
// alone can pass even when a proxy-bound domain cannot be resolved.
func (s *Supervisor) verifyPrimary(ctx context.Context, link uint64, pid int) error {
	return s.checkPrimary(ctx, func() bool {
		select {
		case <-s.stopCh:
			return false
		default:
		}
		return ctx.Err() == nil && pid != 0 && pid == SingboxPID() && link == s.linkGeneration.Load()
	}, func() time.Duration { return masqueExit(ctx, RealityEgressPort, s.primaryExit) })
}

func (s *Supervisor) checkPrimary(ctx context.Context, current func() bool, probe func() time.Duration) error {
	active := s.snapshot().MasqueStatus == "active"
	member := RealityLegTag
	if active {
		member = MasqueEndpoint
	}
	for {
		if !current() {
			return errObsoleteLegDecision
		}
		delay := probe()
		if !current() {
			return errObsoleteLegDecision
		}
		if delay > 0 && (s.masque == nil || s.clash.selected(ctx, ProxySelectorTag, member)) && current() && (!active || s.masqueEnabled()) {
			s.stateMu.Lock()
			if !current() {
				s.stateMu.Unlock()
				return errObsoleteLegDecision
			}
			s.state.StartupMember, s.state.StartupSource = member, "connect-ip-primary"
			if !s.primaryBegan.IsZero() {
				s.state.StartupElapsedMs = time.Since(s.primaryBegan).Milliseconds()
			}
			s.state.LastProbeAt = time.Now()
			s.state.LastProbeVerdict, s.state.LastProbeError = utils.ProbeAlive, ""
			s.state.LastLatencyMs, s.state.ConsecutiveFails, s.state.ConsecutiveOK = int(delay.Milliseconds()), 0, 1
			s.state.LastKeepaliveAt = s.state.LastProbeAt
			s.state.RecordKeepaliveSuccess(int(delay.Milliseconds()))
			s.stateMu.Unlock()
			return nil
		}
		if !active {
			return fmt.Errorf("primary DNS or HTTPS exit unconfirmed")
		}
		if err := s.clash.RetireMasque(true); err != nil {
			return err
		}
		s.recordMasque("fallback")
		active, member = false, RealityLegTag
	}
}

func primaryDeliveryFailed(st *utils.State) bool {
	return st.MasquePrimary && !st.LinkBad && (st.ConsecutiveFails >= 2 || st.KeepaliveFails >= utils.KeepaliveFailThreshold)
}

// Health may only retire a route. Re-enabling always requires a new
// startup check. Recheck the actual exit less frequently than tunnel MTU.
func (s *Supervisor) runMasqueHealth(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	var lastPID, round int
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if s.rebuilding.Load() || s.snapshot().MasqueStatus != "active" {
			continue
		}
		pid := SingboxPID()
		if pid != lastPID {
			lastPID, round = pid, 0
		}
		valid := func() bool { return pid > 0 && ctx.Err() == nil && !s.rebuilding.Load() && pid == SingboxPID() }
		if !valid() {
			continue
		}
		healthy := true
		if s.masqueEnabled() {
			round++
			targets := MasqueTargets()
			switch {
			case round%10 == 0:
				healthy = CheckMasque(ctx, *s.masque, targets).Ready()
			case round%2 == 0:
				healthy = masqueEcho(ctx, targets[2].Port, 1252) > 0
			default:
				healthy = masqueEcho(ctx, targets[3].Port, 1232) > 0
			}
			// A full independent recheck after a miss avoids a second long
			// wait while the operator is already seeing packet loss.
			if !healthy && valid() {
				healthy = CheckMasque(ctx, *s.masque, targets).Ready()
			}
		}
		selector, _ := masqueSelection(s.primaryExit.Is4())
		if s.primaryExit.Is4() && primaryDeliveryFailed(s.snapshot()) {
			healthy = false
		}
		s.masqueMu.Lock()
		if valid() && (!healthy || !s.masqueEnabled() || s.masqueLink.Load() != s.linkGeneration.Load() || !s.clash.selected(ctx, selector, MasqueEndpoint)) {
			if err := s.clash.RetireMasque(s.primaryExit.Is4()); err == nil {
				s.recordMasque("fallback")
				_ = utils.WriteState(s.snapshot())
				log.Print("CONNECT-IP retired until next verified start")
			} else {
				log.Print("CONNECT-IP fallback unconfirmed, will retry")
			}
		}
		s.masqueMu.Unlock()
	}
}

// Only the initial lifecycle owner may change engine contracts. By the
// time workers start, the cache, next replan and launch are one unit.
func (s *Supervisor) startFirstEngine(ctx context.Context, start func(string, bool) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := start(s.configPath, s.masque != nil)
	if err == nil || s.masque == nil || s.masque.Recovery == nil || SingboxPID() != 0 {
		return err
	}
	stopped := func() bool {
		select {
		case <-s.stopCh:
			return true
		default:
			return ctx.Err() != nil
		}
	}
	if stopped() {
		return err
	}
	log.Print("CONNECT-IP engine unavailable, checking the standard configuration")
	plan, replan, e := s.masque.Recovery()
	if e != nil {
		return fmt.Errorf("standard engine recovery preflight: %w", e)
	}
	if stopped() {
		return err
	}
	if e = start(s.configPath, false); e != nil {
		return fmt.Errorf("standard engine recovery: %w", e)
	}
	s.masque = nil
	s.replan = replan
	s.launch.Store(plan)
	s.recordMasque("standard-engine")
	return nil
}
