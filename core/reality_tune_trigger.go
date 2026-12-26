package core

import (
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// TryRealityTune gives a rate comparison or gain sweep exclusive use of
// the local measurement path. The CLI and daemon run in separate processes.
// Closing the returned file releases the lock, including after a crash.
func TryRealityTune() (*os.File, error) {
	path := filepath.Join(utils.MoleDir(), "reality-tune.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	utils.ChownToMoleDirOwner(path)
	return f, nil
}

// A steady link needs only the normal health checks. A ready transition, a
// changed radio channel, or a radio that has renegotiated its own rate by a
// factor of tuneRateStep permits one bulk comparison.
//
// The rate half exists because the channel alone hides the case that actually
// bites: the same AP on the same channel, with the client's transmit rate
// collapsing from 324 to 68 Mbps as the laptop drifts to the edge of
// coverage. Without it the governor measures once when REALITY comes up and
// declares that verdict for the rest of the session — so a link that improved
// stays throttled, and a link that degraded keeps being flooded.
type realityTuneTrigger struct {
	network               string
	ready                 bool
	rate                  int
	at                    time.Time
	retryPending, retried bool
}

const (
	// tuneRateStep is the ratio at which the radio's own rate counts as a
	// different link. Rate adaptation moves the number by a few percent
	// constantly, so anything below this turns the governor into a permanent
	// download test — and every test saturates the link it is measuring.
	tuneRateStep = 2
	// tuneRateMinGap stops the rate trigger from chaining: a sample applies
	// load, load moves the rate, and a new sample would follow immediately.
	tuneRateMinGap    = 8 * time.Minute
	tuneRadioInterval = 5 * time.Minute
)

// Never launch a trial from a minutes-old radio reading. Check sooner on
// recovery or when a single retry comes due between routine polls.
func (t *realityTuneTrigger) pollDue(last, now time.Time) bool {
	return !t.ready || now.Sub(last) >= tuneRadioInterval ||
		t.retryPending && now.Sub(t.at) >= tuneRateMinGap
}

// Restore only a verified network. A zero timestamp lets a large change
// in radio speed since the last session trigger immediate remeasurement.
func (t *realityTuneTrigger) resume(network string, rate int) {
	if network != "" {
		*t = realityTuneTrigger{ready: true, network: network, rate: rate}
	}
}

func (t *realityTuneTrigger) shouldSample(network string, ready bool, rate int, now time.Time) bool {
	if !ready {
		t.ready = false
		return false
	}
	if !t.ready || t.network != network {
		*t = realityTuneTrigger{ready: true, network: network, rate: rate, at: now}
		return true
	}
	if t.retryPending && now.Sub(t.at) >= tuneRateMinGap {
		t.retryPending, t.retried, t.at = false, true, now
		if rate > 0 {
			t.rate = rate
		}
		return true
	}
	if rate <= 0 {
		return false
	}
	if t.rate <= 0 {
		t.rate = rate
		if t.at.IsZero() {
			t.at = now
			return true
		}
		return false
	}
	if now.Sub(t.at) < tuneRateMinGap {
		return false
	}
	if rate >= t.rate*tuneRateStep || rate*tuneRateStep <= t.rate {
		t.rate, t.at, t.retried = rate, now, false
		return true
	}
	return false
}

// A transient failure must not consume the only sample on a new link.
// Reuse the radio gap and allow just one extra download per event.
func (t *realityTuneTrigger) recordComparison(valid bool) {
	t.retryPending = !valid && !t.retried
}
