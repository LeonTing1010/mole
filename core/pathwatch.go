package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// ReachableHostOf probes both address families in parallel and returns the
// one that currently answers. Used at startup (cmd/up.go runDaemon) and at
// runtime (runPathWatch goroutine inside the supervisor).
//
// RTT-2× guard: when both families are alive, the faster one wins — unless
// the slower one is within 2× RTT, in which case the IPv4 preference stays
// in force. The guard prevents flips from transient noise (0.6ms vs 0.8ms
// races every mole up).
func ReachableHostOf(ctx context.Context, hostIPv4, hostIPv6 string, port uint16, timeout time.Duration) (host string, v4RTT, v6RTT time.Duration) {
	empty := func(h string) bool {
		return h == "" || h == "[]" || strings.Trim(h, "[]") == ""
	}
	switch {
	case !empty(hostIPv4) && empty(hostIPv6):
		return hostIPv4, 0, 0
	case empty(hostIPv4) && !empty(hostIPv6):
		return hostIPv6, 0, 0
	case empty(hostIPv4) && empty(hostIPv6):
		return "", 0, 0
	}
	type probeResult struct {
		host string
		ok   bool
		rtt  time.Duration
	}
	probe := func(network, addr string) probeResult {
		start := time.Now()
		pctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		d := net.Dialer{Timeout: timeout}
		c, err := d.DialContext(pctx, network, addr)
		if err != nil {
			return probeResult{rtt: time.Since(start)}
		}
		c.Close()
		return probeResult{ok: true, rtt: time.Since(start)}
	}
	addrV4 := net.JoinHostPort(hostIPv4, strconv.Itoa(int(port)))
	addrV6 := net.JoinHostPort(hostIPv6, strconv.Itoa(int(port)))
	ch := make(chan probeResult, 2)
	go func() {
		r := probe("tcp4", addrV4)
		r.host = hostIPv4
		ch <- r
	}()
	go func() {
		r := probe("tcp6", addrV6)
		r.host = hostIPv6
		ch <- r
	}()
	v4 := <-ch
	v6 := <-ch
	if v4.host == hostIPv6 {
		v4, v6 = v6, v4
	}
	v4RTT, v6RTT = v4.rtt, v6.rtt
	switch {
	case v4.ok && v6.ok:
		if v4.rtt*2 < v6.rtt {
			return hostIPv4, v4RTT, v6RTT
		}
		if v6.rtt*2 < v4.rtt {
			return hostIPv6, v4RTT, v6RTT
		}
		return hostIPv4, v4RTT, v6RTT
	case v4.ok:
		return hostIPv4, v4RTT, v6RTT
	case v6.ok:
		return hostIPv6, v4RTT, v6RTT
	default:
		return hostIPv4, v4RTT, v6RTT
	}
}

// bracketHost wraps an IPv6 literal in [brackets]; IPv4 returned unchanged.
func bracketHost(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

// IsIPv6 reports whether host is an IPv6 literal (with or without brackets).
func IsIPv6(host string) bool {
	return strings.Contains(strings.Trim(host, "[]"), ":")
}

// pathWatchInterval is how often we re-probe both address families at runtime.
// 15 minutes — carriers do not flip QoS blocks on sub-minute timescales, and
// re-generating the sing-box config + restarting the TUN is expensive enough
// that we do not want to churn through it every 30 seconds.
const pathWatchInterval = 15 * time.Minute

// pathWatchHysteresis is the minimum time between path flips. Prevents
// oscillation when both families are borderline — once we commit to one,
// we stay on it for at least this long before entertaining another switch.
const pathWatchHysteresis = 10 * time.Minute

// runPathWatch periodically re-probes both VPS address families and, if
// the currently-active one has become significantly worse, regenerates the
// sing-box config and restarts the tunnel. This is the runtime complement
// to the one-shot ReachableHostOf call at mole-up time.
func (s *Supervisor) runPathWatch(ctx context.Context) {
	if s.serverIP == "" || s.serverIPv6 == "" {
		return // single-stack node — nothing to watch
	}
	lastFlip := time.Now()
	t := time.NewTicker(pathWatchInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-t.C:
		}
		// Hysteresis — skip if we just flipped recently
		if time.Since(lastFlip) < pathWatchHysteresis {
			continue
		}
		s.reprobePath(&lastFlip)
	}
}

// reprobePath does one round of address-family probing and flips the tunnel
// if the other family is both reachable and meaningfully better.
func (s *Supervisor) reprobePath(lastFlip *time.Time) {
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	picked, v4RTT, v6RTT := ReachableHostOf(probeCtx, s.serverIP, s.serverIPv6, s.serverPort, 800*time.Millisecond)
	if picked == "" {
		return // neither reachable — let the probe loop surface that
	}

	// What are we currently using?
	current := s.currentTunnelHost()
	if picked == current {
		return // no change needed
	}

	log.Printf("path-watch: switching tunnel from %s (rtt=%v) → %s (rtt=%v)",
		current, rttLabel(v4RTT, v6RTT, current), picked, rttLabel(v4RTT, v6RTT, picked))

	// 1. Update probeAddr and RealityAddr
	s.pathMu.Lock()
	s.probeAddr = fmt.Sprintf("%s:%d", bracketHost(picked), s.serverPort)
	s.realityAddr = fmt.Sprintf("%s:%d", bracketHost(picked), s.serverPort)
	s.pathMu.Unlock()

	// 2. Patch sing-box config JSON (REALITY outbound server field)
	if err := patchRealityServer(s.configPath, picked); err != nil {
		log.Printf("path-watch: failed to patch sing-box config: %v", err)
		return
	}

	// 3. Restart sing-box to pick up the new server address
	select {
	case s.linkPoke <- struct{}{}:
	default:
	}

	*lastFlip = time.Now()
}

// rttLabel picks the right RTT for display based on whether the host is v4 or v6.
func rttLabel(v4RTT, v6RTT time.Duration, host string) time.Duration {
	if IsIPv6(host) {
		return v6RTT.Round(time.Millisecond)
	}
	return v4RTT.Round(time.Millisecond)
}

// currentTunnelHost reads the REALITY outbound's current server host from
// the sing-box config on disk. This is authoritative — it is what the last
// runDaemon wrote and what runLifecycle will reload after a restart.
func (s *Supervisor) currentTunnelHost() string {
	data, err := os.ReadFile(s.configPath)
	if err != nil {
		return ""
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ""
	}
	outs, ok := cfg["outbounds"].([]any)
	if !ok {
		return ""
	}
	for _, ob := range outs {
		m, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		if t == "vless" && hasRealityTLS(m) {
			host, _ := m["server"].(string)
			return strings.Trim(host, "[]")
		}
	}
	return ""
}

// hasRealityTLS checks whether the outbound's tls config has reality enabled.
func hasRealityTLS(m map[string]any) bool {
	tls, ok := m["tls"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = tls["reality"]
	return ok
}

// patchRealityServer updates the REALITY outbound's server host in the
// sing-box config JSON file. IPv6 literals are wrapped in [brackets] per
// RFC 3986. Atomic write: new bytes land in a temp file before replace.
func patchRealityServer(configPath, newHost string) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	outs, ok := cfg["outbounds"].([]any)
	if !ok {
		return fmt.Errorf("outbounds not found")
	}
	patched := false
	for _, ob := range outs {
		m, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		if t == "vless" && hasRealityTLS(m) {
			m["server"] = bracketHost(newHost)
			patched = true
			break
		}
	}
	if !patched {
		return fmt.Errorf("no REALITY outbound found in config")
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	out = append(out, '\n')
	tmp := configPath + ".tmp"
	if err := os.WriteFile(tmp, out, 0644); err != nil {
		return fmt.Errorf("write temp: %w", err)
	}
	if err := os.Rename(tmp, configPath); err != nil {
		return fmt.Errorf("replace: %w", err)
	}
	return nil
}
