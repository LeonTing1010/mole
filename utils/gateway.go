package utils

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// DefaultGateway returns the IPv4 default gateway and the interface it sits
// behind, as `route -n get default` reports them.
//
// Read from the routing table rather than assumed: the home router is
// 192.168.1.1, a phone hotspot is 192.168.43.1, and the 2026-08-17 session
// spent its first measurements pinging the wrong one.
func DefaultGateway() (gateway, ifname string, err error) {
	return DefaultGatewayContext(context.Background())
}

func DefaultGatewayContext(parent context.Context) (gateway, ifname string, err error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/sbin/route", "-n", "get", "default").Output()
	if ctx.Err() != nil {
		return "", "", fmt.Errorf("route get default: %w", ctx.Err())
	}
	if err != nil {
		return "", "", fmt.Errorf("route get default: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "gateway":
			gateway = strings.TrimSpace(v)
		case "interface":
			ifname = strings.TrimSpace(v)
		}
	}
	if gateway == "" {
		return "", "", fmt.Errorf("no default gateway")
	}
	return gateway, ifname, nil
}

// runWithin runs cmd and kills it past the budget.
