package cmd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

// A separate, unprivileged engine pins each local forwarder to the NEW node.
// Using the active daemon here could accidentally verify the previous server.
type protocolProbe struct {
	server Server
	ports  map[string]int
	cmd    *exec.Cmd
	cancel context.CancelFunc
	done   chan error
	dir    string
	log    *os.File
}

func newProtocolProbe(parent context.Context, srv Server) (*protocolProbe, error) {
	bin, err := exec.LookPath("sing-box")
	if err != nil {
		return nil, fmt.Errorf("protocol verification requires sing-box: %w", err)
	}
	ifi, err := utils.DefaultPhysicalInterface()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "mole-verify-")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	p := &protocolProbe{server: srv, ports: map[string]int{}, cancel: cancel, done: make(chan error, 1), dir: dir}
	ok := false
	defer func() {
		if !ok {
			p.Close()
		}
	}()
	// Pick the reachable address family up front so sing-box outbound URIs
	// point at a path that actually works. linkHost() hard-prefers IPv4, which
	// is exactly wrong when the carrier has dark-poisoned that family on this
	// POP while IPv6 still answers — the Probe method already handles this
	// for the protocol-layer dial, but sing-box was still being fed a URI
	// built on the dead address.
	probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
	host, _, _ := reachableHostOf(probeCtx, srv.IP, srv.IPv6, srv.Port, nodeProbeTimeout)
	probeCancel()
	if host == "" {
		host = serverHost(srv) // static fallback if both are empty
	}

	var inbounds, outbounds, rules []any
	h, r := wantsLegs(srv)
	for _, leg := range []string{"hy2", "reality"} {
		if (leg == "hy2" && !h) || (leg == "reality" && !r) {
			continue
		}
		uri := srv.URIForHost(host)
		if leg == "reality" && !srv.isReality() {
			uri = srv.StandbyURIForHost(host)
		}
		out, err := config.ParseOutbound(uri)
		if err != nil {
			return nil, fmt.Errorf("invalid %s identity", leg)
		}
		out.Tag = "verify-" + leg
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		p.ports[leg] = port
		outbounds = append(outbounds, out)
		inbounds = append(inbounds, map[string]any{"type": "direct", "tag": leg, "listen": "127.0.0.1", "listen_port": port, "override_address": "cloudflare.com", "override_port": 443})
		rules = append(rules, map[string]any{"inbound": []string{leg}, "action": "route", "outbound": out.Tag})
	}
	// Read tuning through the authenticated node loopback, independently of
	// external HTTPS protocol readiness. Older nodes may have no such endpoint.
	if r {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		p.ports["tuning"] = port
		inbounds = append(inbounds, map[string]any{"type": "direct", "tag": "tuning", "listen": "127.0.0.1", "listen_port": port, "override_address": "127.0.0.1", "override_port": 8098})
		rules = append(rules, map[string]any{"inbound": []string{"tuning"}, "action": "route", "outbound": "verify-reality"})
	}
	data, err := json.Marshal(map[string]any{"log": map[string]any{"level": "error"}, "inbounds": inbounds, "outbounds": outbounds, "route": map[string]any{"rules": rules, "default_interface": ifi.Name}})
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "config.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		return nil, err
	}
	p.log, err = os.OpenFile(filepath.Join(dir, "engine.log"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	p.cmd = exec.CommandContext(ctx, bin, "run", "-c", path)
	p.cmd.Stdout = p.log
	p.cmd.Stderr = p.log
	if err = p.cmd.Start(); err != nil {
		p.cmd = nil
		return nil, err
	}
	go func() { p.done <- p.cmd.Wait() }()
	// Only allow the helper to start; this is not node readiness evidence.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		p.cmd = nil
		return nil, fmt.Errorf("verification engine exited before probing")
	case <-time.After(200 * time.Millisecond):
	}
	ok = true
	return p, nil
}

func (p *protocolProbe) Close() {
	p.cancel()
	if p.cmd != nil {
		<-p.done
		p.cmd = nil
	}
	if p.log != nil {
		p.log.Close()
	}
	os.RemoveAll(p.dir)
}

func (p *protocolProbe) Probe(parent context.Context, leg string) legReport {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	// Prefer whichever address family is actually reachable for TCP/443, so
	// we don't probe the IPv4 of a node whose IPv4 path is dark but whose
	// IPv6 path is still perfectly healthy. The reachability probe itself is
	// bound to the physical interface to avoid hairpinning through the tunnel.
	host, _, _ := reachableHostOf(ctx, p.server.IP, p.server.IPv6, p.server.Port, nodeProbeTimeout)
	if host == "" {
		host = serverHost(p.server) // static fallback if both are empty
	}
	addr := net.JoinHostPort(host, strconv.Itoa(int(p.server.Port)))
	var v utils.ProbeVerdict
	var err error
	if leg == "hy2" {
		_, v, err = core.ProbeHy2UDPContext(ctx, addr, p.server.ObfsPassword, nodeProbeTimeout)
	} else {
		_, v, err = core.ProbeTCPContext(ctx, realityAddrFor(p.server, host), nodeProbeTimeout)
	}
	if v != utils.ProbeAlive {
		return legReport{Verdict: v, Err: err, Detail: describeProbeError(err)}
	}
	start := time.Now()
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p.ports[leg])))
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://cloudflare.com/cdn-cgi/trace", nil)
	resp, err := client.Do(req)
	if err != nil {
		return legReport{Verdict: utils.ProbeError, Err: fmt.Errorf("%s authenticated HTTPS request failed", leg), Detail: "authenticated HTTPS request failed"}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || resp.StatusCode != 200 || len(body) == 0 || len(body) > 65536 {
		return legReport{Verdict: utils.ProbeError, Err: fmt.Errorf("invalid HTTPS response (HTTP %d)", resp.StatusCode), Detail: "invalid HTTPS payload"}
	}
	return legReport{Verdict: utils.ProbeAlive, RTT: time.Since(start), Detail: "authenticated HTTPS payload received"}
}

func describeProbeError(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (p *protocolProbe) Tuning(parent context.Context) nodeTuningReport {
	port := p.ports["tuning"]
	if port == 0 {
		return nodeTuningReport{Status: "unobserved"}
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/tuning", port), nil)
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nodeTuningReport{Status: "unobserved"}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || resp.StatusCode != 200 {
		return nodeTuningReport{Status: "unobserved"}
	}
	return decodeNodeTuning(data)
}
