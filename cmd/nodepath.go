package cmd

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

type nodeEndpoint struct {
	uri, addr string
}

func (s Server) hosts() []string {
	var hosts []string
	for _, host := range []string{s.IP, s.IPv6} {
		if host = strings.Trim(host, "[]"); host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

func (s Server) endpoints(leg string) ([]nodeEndpoint, error) {
	var endpoints []nodeEndpoint
	for _, host := range s.hosts() {
		var uri string
		if leg == "reality" && !s.isReality() {
			uri = s.StandbyURIForHost(host)
		} else {
			uri = s.URIForHost(host)
		}
		out, err := config.ParseOutbound(uri)
		if err != nil {
			return nil, fmt.Errorf("invalid %s endpoint", leg)
		}
		endpoints = append(endpoints, nodeEndpoint{uri, net.JoinHostPort(out.Server, strconv.Itoa(int(out.ServerPort)))})
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no %s endpoint configured", leg)
	}
	return endpoints, nil
}

func (s Server) probeEndpoint(ctx context.Context, leg, addr string, timeout time.Duration) (time.Duration, utils.ProbeVerdict, error) {
	if leg == "hy2" {
		return core.ProbeHy2UDPContext(ctx, addr, s.ObfsPassword, timeout)
	}
	return core.ProbeTCPContext(ctx, addr, timeout)
}

// firstReachable checks candidates concurrently and returns the first confirmed
// candidate in configuration order. Cancellation invalidates all results.
func firstReachable[T any](parent context.Context, candidates []T, check func(context.Context, T) bool) (T, bool) {
	var zero T
	if parent.Err() != nil {
		return zero, false
	}
	ctx, cancel := context.WithCancel(parent)
	var pending sync.WaitGroup

	// Start both families now, but consume replies in preference order.
	// A slow secondary cannot delay a successful primary. A quick failure
	// on the primary still leaves the secondary its full probe budget.
	replies := make([]chan bool, len(candidates))
	for i, candidate := range candidates {
		replies[i] = make(chan bool, 1)
		pending.Go(func() { replies[i] <- check(ctx, candidate) })
	}
	winner := -1
	for i, reply := range replies {
		if <-reply {
			winner = i
			break
		}
	}
	cancel()
	pending.Wait()
	if winner >= 0 && parent.Err() == nil {
		return candidates[winner], true
	}
	return zero, false
}

type startupPaths struct {
	masquePrimary bool
	masque        *masqueProfile
	launch        *core.Launch
	webTag        string
	hy2, reality  nodeEndpoint
}

// probeRoundTimeouts — three rounds of increasing budget to cover transient
// uplink jitter. The 800ms fast path catches a healthy link; a single 1500ms
// retry used to be enough for a slow RTT spike; the 2500ms third round exists
// specifically for Wi-Fi reassoc / DHCP re-learn windows where the route to
// the VPS is not yet programmed while the gateway is already reachable.
var probeRoundTimeouts = []time.Duration{800 * time.Millisecond, 1500 * time.Millisecond, 2500 * time.Millisecond}

// A lost first UDP request can otherwise select the secondary address for
// the whole session. Leave the first socket open for late replies and give
// a single additional attempt only the remainder of the same round.
func preferredHY2Reachable(parent context.Context, budget time.Duration, check func(context.Context, time.Duration) bool) bool {
	ctx, cancel := context.WithTimeout(parent, budget)
	var pending sync.WaitGroup
	defer pending.Wait()
	defer cancel()

	deadline, _ := ctx.Deadline()
	results := make(chan bool, 2)
	start := func() {
		pending.Go(func() {
			left := time.Until(deadline)
			results <- left > 0 && ctx.Err() == nil && check(ctx, left)
		})
	}
	start()
	select {
	case ok := <-results:
		return ok && ctx.Err() == nil
	case <-ctx.Done():
		return false
	case <-time.After(250 * time.Millisecond):
	}
	start()
	for range 2 {
		select {
		case ok := <-results:
			if ok {
				return ctx.Err() == nil
			}
		case <-ctx.Done():
			return false
		}
	}
	return false
}

func selectStartupPaths(ctx context.Context, srv Server, probe func(context.Context, string, string, time.Duration) (time.Duration, utils.ProbeVerdict, error)) (startupPaths, error) {
	if err := ctx.Err(); err != nil {
		return startupPaths{}, err
	}
	adaptive := utils.ReadLegMode() == utils.LegAdaptive
	if adaptive && masquePreference(srv) == "primary" {
		return primaryStartup(srv)
	}
	var paths startupPaths
	hy2, reality := wantsLegs(srv)
	var udp, tcp []nodeEndpoint
	var err error
	if hy2 {
		udp, err = srv.endpoints("hy2")
		if err != nil {
			return startupPaths{}, err
		}
	}
	if reality {
		tcp, err = srv.endpoints("reality")
		if err != nil {
			return startupPaths{}, err
		}
	}

	pick := func(leg string, candidates []nodeEndpoint) (nodeEndpoint, bool) {
		for round, timeout := range probeRoundTimeouts {
			picked, ok := firstReachable(ctx, candidates, func(ctx context.Context, candidate nodeEndpoint) bool {
				check := func(ctx context.Context, limit time.Duration) bool {
					_, verdict, _ := probe(ctx, leg, candidate.addr, limit)
					return verdict == utils.ProbeAlive
				}
				if adaptive && leg == "hy2" && round == 0 && len(candidates) == 2 && candidate == candidates[0] {
					return preferredHY2Reachable(ctx, timeout, check)
				}
				return check(ctx, timeout)
			})
			if ok {
				return picked, true
			}
		}
		// Keep the recovery leg configured if only its sibling answers.
		return candidates[0], false
	}

	// A silent UDP path must not consume the TCP path's retry window.
	var pending sync.WaitGroup
	var udpOK, tcpOK bool
	if hy2 {
		pending.Go(func() { paths.hy2, udpOK = pick("hy2", udp) })
	}
	if reality {
		paths.reality, tcpOK = pick("reality", tcp)
	}
	pending.Wait()
	if err := ctx.Err(); err != nil {
		return startupPaths{}, err
	}
	if !udpOK && !tcpOK {
		return startupPaths{}, fmt.Errorf("no reachable protocol endpoint for %s", srv.Name)
	}
	return paths, nil
}
