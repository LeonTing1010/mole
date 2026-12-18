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
		uri := s.URIForHost(host)
		if leg == "reality" && !s.isReality() {
			uri = s.StandbyURIForHost(host)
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
func firstReachable[T any](ctx context.Context, candidates []T, check func(context.Context, T) bool) (T, bool) {
	ctx, cancel := context.WithCancel(ctx)
	var pending sync.WaitGroup
	defer func() {
		cancel()
		pending.Wait()
	}()
	type indexedResult struct {
		i  int
		ok bool
	}
	fanout := make(chan indexedResult, len(candidates))
	for i, candidate := range candidates {
		pending.Add(1)
		go func(i int, candidate T) {
			defer pending.Done()
			fanout <- indexedResult{i, check(ctx, candidate)}
		}(i, candidate)
	}
	// Wait for ALL probes — we don't want a fast-failing family (IPv4, on a
	// route or interface that can't even bind) to short-circuit us before the
	// other family finishes. The 2026-12-16 "static route poisoned" session
	// showed exactly that: IPv4 probe errored in microseconds, then the
	// serial consumer loop hit ctx.Done() before IPv6's ~150ms round trip
	// arrived, so the function returned false even though IPv6 was fully up.
	done := make([]bool, len(candidates))
	for range candidates {
		select {
		case <-ctx.Done():
			break
		case r := <-fanout:
			done[r.i] = r.ok
		}
	}
	for i, ok := range done {
		if ok {
			return candidates[i], true
		}
	}
	var zero T
	return zero, false
}

type startupPaths struct {
	hy2, reality nodeEndpoint
}

// probeRoundTimeouts — three rounds of increasing budget to cover transient
// uplink jitter. The 800ms fast path catches a healthy link; a single 1500ms
// retry used to be enough for a slow RTT spike; the 2500ms third round exists
// specifically for Wi-Fi reassoc / DHCP re-learn windows where the route to
// the VPS is not yet programmed while the gateway is already reachable.
var probeRoundTimeouts = []time.Duration{800 * time.Millisecond, 1500 * time.Millisecond, 2500 * time.Millisecond}

func selectStartupPaths(ctx context.Context, srv Server, probe func(context.Context, string, string, time.Duration) (time.Duration, utils.ProbeVerdict, error)) (startupPaths, error) {
	var paths startupPaths
	hy2, reality := wantsLegs(srv)
	confirmed := false
	for _, leg := range []struct {
		name string
		want bool
		path *nodeEndpoint
	}{{"hy2", hy2, &paths.hy2}, {"reality", reality, &paths.reality}} {
		if !leg.want {
			continue
		}
		candidates, err := srv.endpoints(leg.name)
		if err != nil {
			return startupPaths{}, err
		}
		var picked nodeEndpoint
		ok := false
		for _, timeout := range probeRoundTimeouts {
			picked, ok = firstReachable(ctx, candidates, func(ctx context.Context, candidate nodeEndpoint) bool {
				_, verdict, _ := probe(ctx, leg.name, candidate.addr, timeout)
				return verdict == utils.ProbeAlive
			})
			if ok {
				break
			}
		}
		if ok {
			confirmed = true
		} else {
			// Keep the recovery leg configured when its sibling can start.
			picked = candidates[0]
		}
		*leg.path = picked
	}
	if err := ctx.Err(); err != nil {
		return startupPaths{}, err
	}
	if !confirmed {
		return startupPaths{}, fmt.Errorf("no reachable protocol endpoint for %s", srv.Name)
	}
	return paths, nil
}
