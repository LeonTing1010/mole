package core

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/blake2b"

	"github.com/LeonTing1010/mole/utils"
)

// ipBoundIf is darwin's IP_BOUND_IF (netinet/in.h:432). IPv4-only.
// ip6BoundIf is darwin's IPV6_BOUND_IF (netinet6/in6.h:506). 125, not 25.
// Setting either scopes the socket to one interface, bypassing the routing
// table — the same mechanism sing-box's auto_detect_interface uses to keep
// its own packets out of the TUN it created. Using the IPv4 constant on an
// IPv6 socket (or vice versa) yields EINVAL "invalid argument" from dial.
const (
	ipBoundIf  = 25
	ip6BoundIf = 125
)

// networkFor returns the correct "udp4"/"udp6" or "tcp4"/"tcp6" network
// string for a host:port address. Addresses with brackets are IPv6;
// bare host:port with a colon that isn't bracketed is also IPv6.
func networkFor(addr, base string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return base + "4"
	}
	if strings.Contains(host, ":") {
		return base + "6"
	}
	return base + "4"
}

// ProbeHy2UDP checks whether the hy2/QUIC server at addr is reachable over
// UDP, from OUTSIDE the tunnel.
//
// Two properties are load-bearing; both were violated by the previous
// implementation (diagnosed 2026-07-03, the "走了直连" root-cause session):
//
//  1. The socket is bound to the physical default interface (IP_BOUND_IF).
//     A plain dial gets captured by sing-box's TUN, and — the VPS IP having
//     no direct route rule — rides the hy2 tunnel to the VPS and back to
//     itself. Such a probe measures "can I write into my own tunnel" and
//     stays green through a total path blackout.
//
//  2. The payload is a QUIC long-header packet with an unsupported (GREASE)
//     version, padded to 1200 bytes. RFC 9000 obliges the server to answer
//     with a Version Negotiation packet, so a healthy server RESPONDS
//     (~35 bytes, no crypto, no state). Silence is therefore a signal —
//     path dark — instead of being indistinguishable from health, which is
//     what the old junk-byte probe suffered from (a healthy server dropped
//     the junk silently, so timeout had to be treated as OK and a blackhole
//     could never be seen).
//
// obfsPassword must match the server's salamander key whenever the server runs
// with obfuscation. An obfuscated server deobfuscates every datagram it
// receives before handing it to QUIC, so a bare elicitation packet decodes to
// noise and is dropped without a reply — the probe would report ProbeSilent
// forever and the health verdict would sit at path-blackhole while the tunnel
// carried traffic perfectly well. Empty means the server runs unobfuscated.
//
// Verdicts: response → ProbeAlive (+real RTT); "connection refused" (kernel's
// surfacing of ICMP port unreachable) → ProbeRefused; deadline → ProbeSilent;
// anything preventing the probe from running → ProbeError.
func probeInterface(addr string) (*net.Interface, error) {
	host, _, _ := net.SplitHostPort(addr)
	if net.ParseIP(host).IsLoopback() {
		return nil, nil
	}
	return utils.DefaultPhysicalInterface()
}

func ProbeHy2UDP(addr, obfsPassword string, timeout time.Duration) (time.Duration, utils.ProbeVerdict, error) {
	return ProbeHy2UDPContext(context.Background(), addr, obfsPassword, timeout)
}

func ProbeHy2UDPContext(ctx context.Context, addr, obfsPassword string, timeout time.Duration) (time.Duration, utils.ProbeVerdict, error) {
	ifi, err := probeInterface(addr)
	if err != nil {
		// Not ProbeError: this is the local uplink being gone, which says
		// nothing about the VPS or the path. See utils.ProbeNoLink.
		return 0, utils.ProbeNoLink, fmt.Errorf("no physical interface for direct probe: %w", err)
	}
	conn, err := dialProbe(ctx, "udp", addr, ifi, timeout)
	if err != nil {
		return 0, utils.ProbeError, fmt.Errorf("dial %s: %w", addr, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return 0, utils.ProbeError, err
	}
	start := time.Now()
	if _, err := conn.Write(salamanderObfuscate(vnElicitPacket(), obfsPassword)); err != nil {
		if isRefused(err) {
			return 0, utils.ProbeRefused, fmt.Errorf("write: %w", err)
		}
		return 0, utils.ProbeError, fmt.Errorf("write: %w", err)
	}

	buf := make([]byte, 256)
	_, err = conn.Read(buf)
	rtt := time.Since(start)
	switch {
	case err == nil:
		// Any datagram back from the server (the socket is connected, so only
		// this peer can be the source) proves path + process. We don't insist
		// on strict VN framing — being liberal here can't create a false 🟢
		// about the thing we measure. That also means the reply needs no
		// deobfuscation: its arrival is the entire signal.
		return rtt, utils.ProbeAlive, nil
	case isRefused(err):
		return 0, utils.ProbeRefused, fmt.Errorf("read: %w", err)
	default:
		var nerr net.Error
		if errors.As(err, &nerr) && nerr.Timeout() {
			return 0, utils.ProbeSilent, fmt.Errorf("no response within %s", timeout)
		}
		return 0, utils.ProbeError, fmt.Errorf("read: %w", err)
	}
}

// vnElicitPacket builds a QUIC long-header packet carrying a GREASE version
// (0x1a2a3a4a) with random 8-byte connection IDs, padded to the 1200-byte
// minimum so the server won't discard it. Per RFC 9000 §6 the server must
// answer a version it doesn't support with a Version Negotiation packet.
func vnElicitPacket() []byte {
	pkt := make([]byte, 1200)
	pkt[0] = 0xC0 // long header + fixed bit
	binary.BigEndian.PutUint32(pkt[1:5], 0x1a2a3a4a)
	pkt[5] = 8
	_, _ = rand.Read(pkt[6:14])
	pkt[14] = 8
	_, _ = rand.Read(pkt[15:23])
	return pkt
}

// salamanderSaltLen is the salt hysteria2 prepends to every obfuscated packet.
const salamanderSaltLen = 8

// salamanderObfuscate wraps pkt exactly as hysteria2's salamander obfuscator
// does: a random 8-byte salt, followed by the payload XOR'd with a repeating
// BLAKE2b-256(PSK || salt). Returns pkt untouched when no password is set.
//
// The server applies the inverse before QUIC ever sees the bytes, so getting
// this wrong is indistinguishable from a dead path — which is precisely the
// misreading this function exists to prevent.
func salamanderObfuscate(pkt []byte, password string) []byte {
	if password == "" {
		return pkt
	}
	out := make([]byte, salamanderSaltLen+len(pkt))
	if _, err := rand.Read(out[:salamanderSaltLen]); err != nil {
		return pkt // cannot obfuscate; a silent verdict beats a nil packet
	}
	keyInput := make([]byte, 0, len(password)+salamanderSaltLen)
	keyInput = append(keyInput, password...)
	keyInput = append(keyInput, out[:salamanderSaltLen]...)
	key := blake2b.Sum256(keyInput)
	for i, c := range pkt {
		out[salamanderSaltLen+i] = c ^ key[i%len(key)]
	}
	return out
}

// isRefused reports whether err is the kernel surfacing an ICMP
// port-unreachable on a connected UDP socket.
func isRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		(err != nil && strings.Contains(err.Error(), "connection refused"))
}

// ProbeTCP checks whether something is listening at addr (a REALITY leg on
// TCP/443), from OUTSIDE the tunnel — the same interface binding as
// ProbeHy2UDP, for the same reason: an unbound dial rides the TUN and measures
// the tunnel instead of the node.
//
// What it separates is the pair the Clash delay test collapses into one "503":
// a SYN answered with RST within one RTT (ProbeRefused — the node is up and
// the server is not listening) from a SYN answered by nothing (ProbeSilent —
// the path or the firewall). On 2026-09-05 the node had been refusing TCP/443
// for seventeen hours because sing-box never installed, and every re-test said
// "still will not dial" as if it were waiting on the path. Refused is not a
// waiting kind of failure; it is an instruction to repair the node.
//
// The connection is closed the moment it opens. No TLS, no REALITY handshake —
// the question is whether the port answers, and a full handshake is what the
// keepalive is for.
// DirectIPv6Source returns the source address selected for the node on ifi.
// Connecting a UDP socket here performs route selection without sending data.
func DirectIPv6Source(ctx context.Context, addr string, ifi *net.Interface) (net.IP, error) {
	conn, err := dialProbe(ctx, "udp", addr, ifi, time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ip := conn.LocalAddr().(*net.UDPAddr).IP
	if ip.To4() != nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return nil, fmt.Errorf("no global IPv6 source on %s", ifi.Name)
	}
	return ip, nil
}

func dialProbe(ctx context.Context, transport, addr string, ifi *net.Interface, timeout time.Duration) (net.Conn, error) {
	network := networkFor(addr, transport)
	if ifi == nil {
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, addr)
	}
	optLevel := syscall.IPPROTO_IP
	optName := ipBoundIf
	if strings.HasSuffix(network, "6") {
		optLevel = syscall.IPPROTO_IPV6
		optName = ip6BoundIf
	}
	d := net.Dialer{
		Timeout: timeout,
		Control: func(network, address string, c syscall.RawConn) error {
			var serr error
			if cerr := c.Control(func(fd uintptr) {
				serr = syscall.SetsockoptInt(int(fd), optLevel, optName, ifi.Index)
			}); cerr != nil {
				return cerr
			}
			return serr
		},
	}
	return d.DialContext(ctx, network, addr)
}

func ProbeTCP(addr string, timeout time.Duration) (time.Duration, utils.ProbeVerdict, error) {
	return ProbeTCPContext(context.Background(), addr, timeout)
}

func ProbeTCPContext(ctx context.Context, addr string, timeout time.Duration) (time.Duration, utils.ProbeVerdict, error) {
	ifi, err := probeInterface(addr)
	if err != nil {
		return 0, utils.ProbeNoLink, fmt.Errorf("no physical interface for direct probe: %w", err)
	}
	start := time.Now()
	conn, err := dialProbe(ctx, "tcp", addr, ifi, timeout)
	if err == nil {
		conn.Close()
		return time.Since(start), utils.ProbeAlive, nil
	}
	if isRefused(err) {
		return time.Since(start), utils.ProbeRefused, fmt.Errorf("dial %s: %w", addr, err)
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return 0, utils.ProbeSilent, fmt.Errorf("no SYN-ACK within %s", timeout)
	}
	return 0, utils.ProbeError, fmt.Errorf("dial %s: %w", addr, err)
}
