package core

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Same durable part of the identity as the TCP governor. Never key on RSSI,
// the instantaneous transmit rate, a bare IP, an SSID or a neighboring AP.
func radioSignature(channel, band, width int) string {
	bands := [...]int{0, 2, 5, 6}
	if channel <= 0 || band < 1 || band >= len(bands) || width < 1 || width > 4 {
		return ""
	}
	return fmt.Sprintf("Channel: %d (%dGHz, %dMHz)", channel, bands[band], 20<<(width-1))
}

func gatewayMAC(line, gateway, ifname string) string {
	_, s, ok := strings.Cut(line, "("+gateway+") at ")
	fields := strings.Fields(s)
	if !ok || len(fields) < 3 || fields[1] != "on" || fields[2] != ifname {
		return ""
	}
	return canonicalGateway(fields[0])
}

func canonicalGateway(addr string) string {
	parts := strings.Split(addr, ":")
	if len(parts) != 6 {
		return ""
	}
	for i, p := range parts {
		if len(p) == 1 {
			parts[i] = "0" + p
		}
	}
	mac, err := net.ParseMAC(strings.Join(parts, ":"))
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
		return ""
	}
	return mac.String()
}

func gatewayAddress(ctx context.Context, gateway, ifname string) string {
	out, err := exec.CommandContext(ctx, "/usr/sbin/arp", "-n", "-i", ifname, gateway).Output()
	if err == nil {
		if mac := gatewayMAC(string(out), gateway, ifname); mac != "" {
			return mac
		}
	}
	// Darwin may have a confirmed, DHCP-resolved gateway even when a
	// single-entry ARP read has no result. Query only the primary service.
	read := func(name string) string {
		cmd := exec.CommandContext(ctx, "/usr/sbin/scutil")
		cmd.Stdin = strings.NewReader("show State:/Network/" + name + "/IPv4\nquit\n")
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return string(out)
	}
	main := read("Global")
	if networkProperty(main, "PrimaryInterface") != ifname || networkProperty(main, "Router") != gateway {
		return ""
	}
	service := networkProperty(main, "PrimaryService")
	if len(service) != 36 || strings.Trim(service, "abcdefABCDEF0123456789-") != "" {
		return ""
	}
	return resolvedRouter(read("Service/"+service), gateway, ifname)
}

func networkProperty(data, key string) string {
	for line := range strings.SplitSeq(data, "\n") {
		if value, ok := strings.CutPrefix(line, "  "+key+" : "); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func resolvedRouter(data, gateway, ifname string) string {
	if networkProperty(data, "Router") != gateway || networkProperty(data, "ARPResolvedIPAddress") != gateway ||
		networkProperty(data, "InterfaceName") != ifname || networkProperty(data, "ConfirmedInterfaceName") != ifname {
		return ""
	}
	return canonicalGateway(networkProperty(data, "ARPResolvedHardwareAddress"))
}

// StartupNetworkKey is time-bounded even when the OS radio service stalls.
// A blank identity disables persistent reuse. Re-read it after calibration.
func StartupNetworkKey(parent context.Context) string {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	gateway, ifname, err := utils.DefaultGatewayContext(ctx)
	if err != nil || ifname == "" || net.ParseIP(gateway).To4() == nil {
		return ""
	}
	type radio struct {
		signature string
		ok        bool
	}
	ready := make(chan radio, 1)
	go func() { s, ok := startupRadio(ifname); ready <- radio{s, ok} }()
	address := gatewayAddress(ctx, gateway, ifname)
	if address == "" {
		return ""
	}
	select {
	case <-ctx.Done():
		return ""
	case r := <-ready:
		if !r.ok || ctx.Err() != nil {
			return ""
		}
		return ifname + "/" + address + "/" + r.signature
	}
}
