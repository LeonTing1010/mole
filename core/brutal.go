package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// TCP Brutal on the REALITY leg — the client half. The node side, and the
// measurements behind it, are in cmd/brutal.go.

// BrutalKeeperPort is where the node's mole-brutal-keeper listens, on the
// node's own loopback — and, mirrored, where this client listens for the
// forwarder that reaches it. Reachable from here only THROUGH the tunnel: a
// connection to 127.0.0.1:8098 here is carried by the REALITY leg and dialled
// by the node's sing-box to itself, which is what makes an unauthenticated
// endpoint safe. Nothing outside the authenticated leg can name it.
const BrutalKeeperPort = 8098

// BrutalInboundTag names the fixed forwarder that carries this. It is bound to
// the REALITY leg by a route rule rather than by the proxy selector, so the
// rate travels over the leg it describes even while traffic is on the hy2
// ladder.
const BrutalInboundTag = "brutal-in"

// BrutalRatePort is a second forwarder to the same keeper, carried by the
// REALITY leg but deliberately WITHOUT multiplex.
//
// The rate push has to happen before the client's mux pool exists, because TCP
// Brutal classifies new sockets only: a session opened while the node still had
// no rule stays on the kernel default (bbr) for its whole life. With the push on
// the multiplexed forwarder, its own dial could become the pool's first session
// and pin the entire tunnel to bbr. A dedicated non-mux channel keeps that dial
// out of the pool, so the pool's sockets are all created after the rule exists.
const BrutalRatePort = 8097

// BrutalRateInboundTag names that forwarder.
const BrutalRateInboundTag = "brutal-rate-in"

// RealityRateLegTag is the REALITY outbound used only by the rate channel. Same
// server and credentials as RealityLegTag, no multiplex.
const RealityRateLegTag = "proxy-reality-rate"

// LegGatePort is the mirror of BrutalKeeperPort for the OTHER leg. It reaches
// the same keeper on the same node — the only difference is the route rule
// that carries it, which is pinned to the hy2 ladder instead of REALITY.
//
// It exists so the failover gate can measure both legs with ONE instrument.
// Until 2026-09-12 it could not: the REALITY arm was the observed fresh-dial
// record of real user connections, while the hy2 arm was a single
// clash.TestDelay — a handshake against a URL sing-box 1.13 does not even
// honour (see PushBrutalRate). Same 1000ms threshold, two different exams, and
// the easy one was hy2's. The gate fired fourteen times on the evening of
// 2026-09-12, each time moving traffic onto the ladder because it "dialled
// clean" in 345-752ms; measured the same minute with one instrument, REALITY
// answered in 0.64-0.95s against hy2's 2.3-7.2s and won every pairing.
//
// A probe that flatters one side of a comparison is worse than no probe: it
// does not fail to choose, it chooses wrongly and logs a reason.
const LegGatePort = 8099

// LegGateInboundTag names that forwarder.
const LegGateInboundTag = "gate-hy2-in"

// LegProbe opens ONE fresh connection to the node's keeper through whichever
// leg the given local port is routed over, and reports how long the whole
// exchange took. Connection reuse is off (see brutalGET), so every call pays
// the handshake — which is the thing the fresh-dial arm is counting, and
// therefore the thing the other leg has to be judged on too.
func LegProbe(port, timeoutMs int) (time.Duration, error) {
	return legProbeContext(context.Background(), port, timeoutMs)
}

func legProbeContext(ctx context.Context, port, timeoutMs int) (time.Duration, error) {
	start := time.Now()
	res, err := keeperGET(ctx, fmt.Sprintf("http://127.0.0.1:%d/reachable", port), timeoutMs)
	var status *keeperHTTPError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		// Older nodes have only /health. Keep their stricter pacing check.
		_, err = keeperGET(ctx, fmt.Sprintf("http://127.0.0.1:%d/health", port), timeoutMs)
	} else if err == nil && !res.Reachable {
		err = fmt.Errorf("keeper did not confirm transport delivery")
	}
	return time.Since(start), err
}

// BrutalResult is what the keeper says it did. Applied is the number of peer
// addresses it actually installed a pacing rule for; zero means the rate was
// received and NOT applied, which is a different failure from not being heard
// at all and is the one worth naming in a log.
type BrutalResult struct {
	Reachable bool
	Rate      int
	Gain      int
	Applied   int
	Peers     int
	Detail    string
}

// PushBrutalRateVia is PushBrutalRate through an arbitrary local forwarder.
// The startup pre-flight uses it because the production forwarder does not
// exist yet: its whole job is to install the rule before the first engine
// session is dialled.
func PushBrutalRateVia(port, mbps, timeoutMs int) (BrutalResult, error) {
	return PushBrutalRateViaWithGain(port, mbps, 0, timeoutMs)
}

// PushBrutalRateViaWithGain pushes rate AND cwnd_gain together via a single
// keeper call through an arbitrary local forwarder. gain=0 skips the gain
// parameter (keeper uses its built-in default).
func PushBrutalRateViaWithGain(port, mbps, gain, timeoutMs int) (BrutalResult, error) {
	return brutalGET(brutalRateURLAt(port, mbps, gain), timeoutMs)
}

// brutalRateURLAt builds the /rate URL with optional gain. gain=0 omits the param.
func brutalRateURLAt(port, mbps, gain int) string {
	if gain > 0 {
		return fmt.Sprintf("http://127.0.0.1:%d/rate?mbps=%d&gain=%d", port, mbps, gain)
	}
	return fmt.Sprintf("http://127.0.0.1:%d/rate?mbps=%d", port, mbps)
}

// KeeperGain reads the current gain when gain is zero. A write must be
// acknowledged at the requested gain before it can qualify a sample.
func KeeperGain(ctx context.Context, base string, gain int) (BrutalResult, error) {
	url := base + "/gain"
	if gain != 0 {
		url += "?g=" + strconv.Itoa(gain)
	}
	res, err := keeperGET(ctx, url, 5000)
	if err == nil && (res.Applied == 0 || res.Rate < 1 || res.Rate > 10000 ||
		res.Gain < 5 || res.Gain > 80 || gain != 0 && res.Gain != gain) {
		err = fmt.Errorf("keeper did not confirm pacing (rate=%d, gain=%d, applied=%d)", res.Rate, res.Gain, res.Applied)
	}
	return res, err
}

func brutalGET(url string, timeoutMs int) (BrutalResult, error) {
	return keeperGET(context.Background(), url, timeoutMs)
}

func keeperGET(ctx context.Context, url string, timeoutMs int) (BrutalResult, error) {
	var res BrutalResult
	client := &http.Client{
		Timeout: time.Duration(timeoutMs) * time.Millisecond,
		// One connection per push, closed after. The forwarder is a tunnel to
		// the far side of a leg that may be the very thing failing; a pooled
		// socket held open across pushes would report a stale success.
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return res, err
	}
	resp, err := fixedMeasurementClient(client).Do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (8<<10)+1))
	if err != nil {
		return res, fmt.Errorf("keeper body incomplete: %w", err)
	}
	if len(body) > 8<<10 {
		return res, fmt.Errorf("keeper body exceeds 8 KiB")
	}
	res, err = parseBrutalReply(string(body))
	if resp.StatusCode != http.StatusOK {
		if res.Detail == "" {
			res.Detail = strings.TrimSpace(string(body))
		}
		return res, &keeperHTTPError{Status: resp.StatusCode, Detail: res.Detail}
	}
	return res, err
}

type keeperHTTPError struct {
	Status int
	Detail string
}

func (e *keeperHTTPError) Error() string {
	return fmt.Sprintf("keeper HTTP %d: %s", e.Status, e.Detail)
}

// parseBrutalReply reads the keeper's key=value lines. Unknown keys are
// ignored so the node can grow a field without this end needing to agree.
func parseBrutalReply(body string) (BrutalResult, error) {
	var res BrutalResult
	// All three counters are required, including valid zeroes. Older
	// keepers and reachability probes omit gain.
	fields := map[string]*int{"rate": &res.Rate, "peers": &res.Peers, "applied": &res.Applied, "gain": &res.Gain}
	for line := range strings.SplitSeq(body, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "reachable":
			res.Reachable = v == "1"
		case "detail":
			res.Detail = v
		default:
			dest, known := fields[k]
			if !known {
				continue
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || dest == nil {
				return res, fmt.Errorf("keeper invalid or repeated %s", k)
			}
			*dest = n
			fields[k] = nil
		}
	}
	if fields["rate"] != nil || fields["peers"] != nil || fields["applied"] != nil {
		return res, fmt.Errorf("keeper reply missing rate/applied/peers")
	}
	return res, nil
}

// legGateOpen says whether the fresh-dial verdict should be taken to the
// comparative leg test at all.
//
// It used to require the out-of-tunnel UDP probe alive as well, and that was
// the hole item 44 predicted: when UDP is what the path is treating, the
// probe is silent for exactly as long as the outage, and the gate never
// opened — 2026-09-06 22:15–22:19, 13 of 16 new connections dead on hy2,
// probe silent, no move, while REALITY dialled in 0.33s. With a second leg
// the test itself is the proof: an idle leg that dials clean says the host
// and the route are up, which a lost datagram cannot refute. Without one
// there is nothing to test and the probe is the only word on the route.
//
// `failing` is State.DialFails() past its threshold, i.e. new connections that
// carried NOTHING — never the merely-slow ones that State.DialBad also counts.
// A slow dial is worth reporting but not worth moving the leg for; see
// State.DialFails for the 2026-10-14 evening that turned on this distinction.
func legGateOpen(failing, probeAlive, hasReality bool) bool {
	return failing && (probeAlive || hasReality)
}
