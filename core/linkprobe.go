package core

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Gateway-echo cadence. Five seconds fills the LinkWindow in a minute, and one
// echo every five seconds is far below the 2 pps at which a home router's ICMP
// rate limiter starts inventing loss (measured 2026-08-22: `ping -i 0.2` alone
// produced 50% loss on a clean link).
const (
	linkProbeEvery   = 5 * time.Second
	linkProbeTimeout = 1500 * time.Millisecond
)

// runLinkProbe echoes the default gateway on the existing timer. The uplink
// watcher invalidates the current target on a physical-link change; failures
// also refresh the route before counting loss, covering route-only changes.
// Healthy steady state does not require another route lookup.
func (s *Supervisor) runLinkProbe(ctx context.Context) {
	target, _ := s.refreshLinkProbeTarget(linkProbeTarget{}, utils.DefaultGateway)
	t := time.NewTicker(linkProbeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-t.C:
		}
		if target.gateway == "" || target.generation != s.linkGeneration.Load() {
			next, current := s.refreshLinkProbeTarget(target, utils.DefaultGateway)
			if !current {
				continue
			}
			target = next
			if target.gateway == "" {
				continue
			}
		}
		rtt, err := echoGateway(target.gateway, target.ifname, linkProbeTimeout)
		if err != nil {
			next, current := s.refreshLinkProbeTarget(target, utils.DefaultGateway)
			if !current {
				continue
			}
			changed := next != target
			target = next
			if changed || !isEchoTimeout(err) {
				// A different route or socket error is not a lost echo
				// on the current gateway.
				continue
			}
		}
		s.recordLinkProbe(target, rtt, err == nil)
	}
}

// linkBad reports the latched local-link verdict.
func (s *Supervisor) linkBad() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.state.LinkBad
}

// echoGateway sends one ICMP echo to gw from a socket bound to ifname and
// waits for the reply. Returns the RTT, or a timeout error when nothing came
// back within the budget.
//
// A datagram ICMP socket (SOCK_DGRAM/IPPROTO_ICMP) is used first: darwin allows
// it unprivileged and it needs no IP header handling on send. The daemon runs
// as root, so a raw socket is the fallback rather than the rule.
func echoGateway(gw, ifname string, timeout time.Duration) (time.Duration, error) {
	dst := net.ParseIP(gw).To4()
	if dst == nil {
		return 0, fmt.Errorf("gateway %q is not IPv4", gw)
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_ICMP)
	if err != nil {
		fd, err = syscall.Socket(syscall.AF_INET, syscall.SOCK_RAW, syscall.IPPROTO_ICMP)
		if err != nil {
			return 0, fmt.Errorf("icmp socket: %w", err)
		}
	}
	defer syscall.Close(fd)
	if ifname != "" {
		ifi, err := net.InterfaceByName(ifname)
		if err != nil {
			return 0, err
		}
		if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, ipBoundIf, ifi.Index); err != nil {
			return 0, fmt.Errorf("bind gateway probe to %s: %w", ifname, err)
		}
	}
	stamp := uint64(time.Now().UnixNano())
	id, seq := uint16(stamp), uint16(stamp>>16)
	pkt := make([]byte, 8+16)
	pkt[0] = 8 // echo request
	binary.BigEndian.PutUint16(pkt[4:6], id)
	binary.BigEndian.PutUint16(pkt[6:8], seq)
	binary.BigEndian.PutUint64(pkt[8:16], stamp)
	binary.BigEndian.PutUint16(pkt[2:4], icmpChecksum(pkt))

	sa := &syscall.SockaddrInet4{}
	copy(sa.Addr[:], dst)
	start := time.Now()
	if err := syscall.Sendto(fd, pkt, 0, sa); err != nil {
		// On macOS a datagram send can report no route while the system
		// ping on the very same interface still works. No packet left the
		// socket. Confirm the loss within the original time budget.
		if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
			return pingGateway(dst.String(), ifname, timeout-time.Since(start))
		}
		return 0, fmt.Errorf("icmp send: %w", err)
	}
	buf := make([]byte, 1500)
	deadline := start.Add(timeout)
	for {
		// An unrelated ICMP packet must not restart the receive budget.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, errEchoTimeout
		}
		tv := syscall.NsecToTimeval(remaining.Nanoseconds())
		if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
			return 0, fmt.Errorf("set gateway probe timeout: %w", err)
		}
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				return 0, errEchoTimeout
			}
			return 0, fmt.Errorf("icmp recv: %w", err)
		}
		b := buf[:n]
		// darwin hands the IPv4 header back on both socket types.
		if len(b) >= 20 && b[0]>>4 == 4 {
			ihl := int(b[0]&0x0f) * 4
			if len(b) < ihl+8 {
				continue
			}
			b = b[ihl:]
		}
		if len(b) >= 8 && b[0] == 0 && binary.BigEndian.Uint16(b[6:8]) == seq {
			// The kernel rewrites the identifier on datagram ICMP sockets, so
			// only the sequence is matched.
			return time.Since(start), nil
		}
	}
}

// Only a rejected send gets a second opinion. A sent but unanswered echo
// is already a measurement and must never be retried to mask packet loss.
func pingGateway(gw, ifname string, remaining time.Duration) (time.Duration, error) {
	if remaining < time.Millisecond || ifname == "" {
		return 0, errEchoTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), remaining)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/sbin/ping", "-n", "-q", "-c", "1", "-b", ifname, "-W", strconv.FormatInt(remaining.Milliseconds(), 10), gw)
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil || cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 2 {
			return 0, errEchoTimeout
		}
		return 0, fmt.Errorf("gateway ping: %w", err)
	}
	return pingRTT(string(out))
}

// With one reply, the minimum is the packet RTT. Process startup time
// would skew the local-link median under CPU load.
func pingRTT(output string) (time.Duration, error) {
	_, summary, ok := strings.Cut(output, "min/avg/max/stddev = ")
	value, _, found := strings.Cut(summary, "/")
	if ok && found {
		if rtt, err := time.ParseDuration(value + "ms"); err == nil && rtt >= 0 {
			return rtt, nil
		}
	}
	return 0, fmt.Errorf("gateway ping returned no RTT")
}

var errEchoTimeout = errors.New("no echo reply within budget")

func isEchoTimeout(err error) bool { return errors.Is(err, errEchoTimeout) }

func icmpChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// logWiFiPHY records the radio's own view once per bad stretch: channel,
// signal, noise and the current transmit rate. This is the evidence that
// separates "my Wi-Fi is bad" from "a neighbour is on my channel" — on
// 2026-08-27 the answer was a -67dBm neighbour on the same channel as our
// -71dBm link, and on 2026-09-01 a PHY rate flapping 51<->97 Mbps. It is
// sampled here rather than on a timer because system_profiler costs a second
// of CPU, which is nothing once an episode and everything every five seconds.
func (s *Supervisor) logWiFiPHY(generation uint64) {
	phy := readWiFiPHY(context.Background())
	if s.recordLinkPHY(generation, phy) {
		log.Printf("link: radio says %s", phy)
	}
}

// readWiFiPHY returns the radio's own short report, or "" when it cannot be
// read (no Wi-Fi interface, or system_profiler failed). Callers that only need
// to notice a change should compare wifiLinkSignature of the result.
func readWiFiPHY(parent context.Context) string {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/system_profiler", "SPAirPortDataType").Output()
	if err != nil {
		return ""
	}
	var keep []string
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		for _, k := range []string{"Channel:", "Signal / Noise:", "Transmit Rate:", "PHY Mode:"} {
			if strings.HasPrefix(t, k) {
				keep = append(keep, t)
				break
			}
		}
		if len(keep) >= 4 {
			break
		}
	}
	return strings.Join(keep, "; ")
}

// wifiLinkSignature reduces a radio report to the part that changes when the
// path does: band and channel. Transmit rate and signal strength are dropped
// deliberately — rate adaptation moves them constantly, so keeping them would
// make every sample look like a link change and reset the governor on noise.
func wifiLinkSignature(phy string) string {
	for _, part := range strings.Split(phy, "; ") {
		if strings.HasPrefix(part, "Channel:") {
			return part
		}
	}
	return ""
}

// wifiTransmitRate is the radio's own negotiated rate in Mbps, or 0 when the
// report does not carry one. It is the only number that moves before the
// tunnel does when the local link renegotiates, which is why the rate governor
// watches it: a link that just went from 68 to 324 Mbps has room the previous
// measurement could not have seen.
func wifiTransmitRate(phy string) int {
	for _, part := range strings.Split(phy, "; ") {
		rest, ok := strings.CutPrefix(part, "Transmit Rate:")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(rest))
		if err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// RealityNetworkKey identifies a local link for a saved tuning result. LANs
// frequently reuse the same IP range, so an unknown gateway MAC disables reuse.
func RealityNetworkKey(parent context.Context) string {
	return realityNetworkKey(parent, readWiFiPHY(parent))
}

func realityNetworkKey(parent context.Context, phy string) string {
	gateway, ifname, err := utils.DefaultGateway()
	if err != nil || ifname == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/arp", "-n", "-i", ifname, gateway).Output()
	if err != nil {
		return ""
	}
	_, address, ok := strings.Cut(string(out), " at ")
	fields := strings.Fields(address)
	if !ok || len(fields) == 0 {
		return ""
	}
	mac, err := net.ParseMAC(fields[0])
	if err != nil {
		return ""
	}
	return ifname + "/" + mac.String() + "/" + wifiLinkSignature(phy)
}
