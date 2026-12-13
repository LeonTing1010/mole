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
	results := make([]chan bool, len(candidates))
	for i, candidate := range candidates {
		results[i] = make(chan bool, 1)
		pending.Add(1)
		go func(result chan<- bool) {
			defer pending.Done()
			result <- check(ctx, candidate)
		}(results[i])
	}
	for i, result := range results {
		select {
		case <-ctx.Done():
		case ok := <-result:
			if ok && ctx.Err() == nil {
				return candidates[i], true
			}
			continue
		}
		break
	}
	var zero T
	return zero, false
}

type startupPaths struct {
	hy2, reality nodeEndpoint
}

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
		picked, ok := firstReachable(ctx, candidates, func(ctx context.Context, candidate nodeEndpoint) bool {
			_, verdict, _ := probe(ctx, leg.name, candidate.addr, 800*time.Millisecond)
			return verdict == utils.ProbeAlive
		})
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
